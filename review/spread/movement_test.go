package spread

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/roles"
)

// Use the same pinned objects as the mirror readers, without a working tree.
func movementRepo(t *testing.T) (write func(string, string), remove func(string), commit func() string, git func(...string) ([]byte, error)) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	write = func(name, content string) {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remove = func(name string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	commit = func() string {
		run("add", "-A")
		run("commit", "-qm", "step")
		return run("rev-parse", "HEAD")
	}
	git = func(args ...string) ([]byte, error) {
		cmd := exec.Command("git", append([]string{"--git-dir", filepath.Join(dir, ".git")}, args...)...)
		cmd.Dir = filepath.Dir(dir)
		return cmd.Output()
	}
	return
}

func changedNames(paths []ChangedPath) []string {
	var names []string
	for _, p := range paths {
		names = append(names, p.Path)
	}
	return names
}

// Reject basename-based matching, arbitrary equal-blob matches, interpreting
// a copy as a move, dropping edits in a split, and ignoring unmatched deletes.
func TestTreeMovement(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	const edited = "edited one\nedited two\nedited three\nedited four\nedited five\nold tail\n"
	const ambiguous = "ambiguous one\nambiguous two\nambiguous three\nambiguous four\n"
	const extracted = "extract one\nextract two\n\nextract three\nextract four\n"
	const copyText = "copy one\ncopy two\ncopy three\ncopy four\n"
	for p, content := range map[string]string{
		"binary old\n.bin": "\x00binary", "before.go": edited,
		"amb/a.go": ambiguous, "amb/b.go": ambiguous,
		"copy.go": copyText, "split.go": "kept\n" + extracted + "old setting\n", "deleted.go": "deleted\n",
	} {
		write(p, content)
	}
	base := commit()
	for _, p := range []string{"binary old\n.bin", "before.go", "amb/a.go", "amb/b.go", "deleted.go"} {
		remove(p)
	}
	for p, content := range map[string]string{
		"binary new\t.bin": "\x00binary", "after.go": strings.Replace(edited, "old tail", "new tail", 1),
		"amb/c.go": ambiguous, "amb/d.go": ambiguous,
		"copy2.go": copyText, "split.go": "kept\nnew setting\n", "parts/extracted.go": extracted + "new interface\n",
	} {
		write(p, content)
	}
	head := commit()
	got, err := MeasureHead(git, base, head, testClass, Defaults())
	if err != nil {
		t.Fatal(err)
	}
	wantMoves := []Move{newMove("before.go", "after.go", true), newMove("binary old\n.bin", "binary new\t.bin", false)}
	wantSplit := []Split{{Source: "split.go", SourceDir: ".", Retained: true, Destinations: []string{"parts/extracted.go"}, ExtractionDirs: []string{"parts"}}}
	if !reflect.DeepEqual(got.Structure.Moves, wantMoves) || !reflect.DeepEqual(got.Structure.Splits, wantSplit) || !slices.Equal(got.Structure.Deletions, []string{"amb/a.go", "amb/b.go", "deleted.go"}) {
		t.Fatalf("structure = %+v", got.Structure)
	}
	wantRemaining := []string{"after.go", "amb/a.go", "amb/b.go", "amb/c.go", "amb/d.go", "copy2.go", "deleted.go", "parts/extracted.go", "split.go"}
	if !slices.Equal(changedNames(got.RemainingPaths), wantRemaining) || len(got.Paths) != 12 {
		t.Fatalf("paths = %v, remaining = %v", got.Paths, got.RemainingPaths)
	}
	facts, err := readTreeChange(git, base, head, testClass)
	if err != nil {
		t.Fatal(err)
	}
	var renameHunks []gitdiff.Hunk
	for _, h := range facts.hunks {
		if h.path() == "after.go" {
			renameHunks = append(renameHunks, h.Hunk)
		}
	}
	if len(renameHunks) != 1 || renameHunks[0].Old.Path != "before.go" {
		t.Fatalf("edited rename hunks = %+v", renameHunks)
	}
	sites := slices.Collect(pairedLines(renameHunks[0]))
	wantSites := []Site{{Path: "after.go", OldLine: 6, NewLine: 6, Before: "old tail", After: "new tail"}}
	if !slices.Equal(sites, wantSites) {
		t.Fatalf("edited rename pairing = %+v, want %+v", sites, wantSites)
	}
	steps, err := ReadWindow(git, head, 1, testClass)
	if err != nil || len(steps) != 1 || !reflect.DeepEqual(steps[0].Structure, got.Structure) || !slices.Equal(steps[0].RemainingPaths, got.RemainingPaths) {
		t.Fatalf("window step = %+v, %v", steps, err)
	}
}

// A move with only import edits has no support, including in tests. Real
// edits in the same original hunk retain their own pair and line numbers.
func TestDirectoryMovementSpread(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	write("old/a.go", "a contents\n")
	write("old/b.go", "b contents\n")
	var callers []string
	for i := range 12 {
		p := fmt.Sprintf("caller%d_test.go", i)
		callers = append(callers, p)
		write(p, "import \"module/old\"\ntimeout(old)\n")
	}
	base := commit()
	remove("old/a.go")
	remove("old/b.go")
	write("new/a.go", "a contents\n")
	write("new/b.go", "b contents\n")
	for _, p := range callers {
		write(p, "import \"module/new\"\ntimeout(old)\n")
	}
	pure := commit()
	settings := Defaults()
	settings.Window, settings.Stride, settings.TogetherCount, settings.TestCount = 2, 1, 2, 2
	measure := func(end string) Head {
		t.Helper()
		h, err := MeasureHead(git, base, end, testClass, settings)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	got := measure(pure)
	if len(got.Paths) != 16 || len(got.RemainingPaths) != 0 || len(got.Candidates) != 0 || len(got.Structure.NameEdits) != 12 || !reflect.DeepEqual(got.Structure.Directories, []DirectoryMove{{"old", "new"}}) {
		t.Fatalf("pure move = %+v", got)
	}
	group := roles.DecisionGroup{Decision: "Update moved imports"}
	for _, path := range callers[:3] {
		group.Sites = append(group.Sites, roles.DecisionSite{Path: path, Line: 1})
	}
	account := CaptureAuthorAccount([]roles.DecisionGroup{group}, func(roles.DecisionSite) string { return `import "module/new"` })
	account.Revision = pure
	checked, err := MeasureHead(git, base, pure, testClass, settings, account)
	if err != nil || len(checked.Candidates) != 0 || len(checked.Discarded) != len(group.Sites) {
		t.Fatalf("cited name substitutions = %+v, %v", checked, err)
	}
	write(callers[0], "import \"module/new\"\ntimeout(new)\n")
	mixed := commit()
	got = measure(mixed)
	if !slices.Equal(changedNames(got.RemainingPaths), callers[:1]) || len(got.Candidates) != 0 || len(got.Structure.NameEdits) != 12 {
		t.Fatalf("mixed move = %+v", got)
	}
	steps, err := ReadWindow(git, mixed, 2, testClass)
	if err != nil {
		t.Fatal(err)
	}
	steps[0].Cost = Cost{Dollars: new(2.5), Attempts: new(1), FixRounds: new(0)}
	w, err := MeasureWindow(steps, settings)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.Files[Total].Counts, []int{0, 1}) || !slices.Equal(w.Files[Maintenance].Counts, []int{0, 1}) || len(w.Changes[0].Paths) != 16 || *w.Changes[0].Cost.Dollars != 2.5 || len(w.Changes[0].TestEdits) != 0 {
		t.Fatalf("window = %+v", w)
	}
	for _, p := range callers[1:4] {
		write(p, "import \"module/new\"\ntimeout(new)\n")
	}
	repeated := commit()
	got = measure(repeated)
	if len(got.Candidates) != 1 || got.Candidates[0].FileCount != 4 || got.Candidates[0].Edit != (Edit{"old", "new"}) {
		t.Fatalf("repeated edit = %+v", got)
	}
	for _, site := range got.Candidates[0].Sites {
		if site.OldLine != 2 || site.NewLine != 2 {
			t.Fatalf("site = %+v", site)
		}
	}
	account.Revision = repeated
	checked, err = MeasureHead(git, base, repeated, testClass, settings, account)
	if err != nil || len(checked.Candidates) != 1 || checked.Candidates[0].Kind == AuthorDecision || len(checked.Discarded) != len(group.Sites) {
		t.Fatalf("cited name substitutions in paths with real edits = %+v, %v", checked, err)
	}
	surviving, err := SurvivingHead(git, base, repeated, testClass, settings, map[string]bool{got.Candidates[0].ID: true})
	if err != nil || !reflect.DeepEqual(got, surviving) {
		t.Fatalf("surviving = %+v, %v", surviving, err)
	}
}

// A directory with an unchanged direct file or a destination that already
// holds another file cannot supply a whole-directory name substitution.
func TestDirectoryMoveInventoryAndBoundaries(t *testing.T) {
	moves := []Move{newMove("old/a.go", "new/a.go", false)}
	before := map[string][]string{"old": {"old/a.go"}}
	after := map[string][]string{"new": {"new/a.go"}}
	if got := directoryMoves(moves, before, after); !slices.Equal(got, []DirectoryMove{{"old", "new"}}) {
		t.Fatalf("whole directory move = %v", got)
	}
	before["new"] = []string{"new/existing.go"}
	after["new"] = append(after["new"], "new/existing.go")
	if got := directoryMoves(moves, before, after); len(got) != 0 {
		t.Fatalf("move into occupied directory = %v", got)
	}
	delete(before, "new")
	after["new"] = after["new"][:1]
	before["old"] = append(before["old"], "old/remaining.go")
	after["old"] = []string{"old/remaining.go"}
	if got := directoryMoves(moves, before, after); len(got) != 0 {
		t.Fatalf("partial directory move = %v", got)
	}
	for _, tt := range []struct {
		before, after string
		want          bool
	}{
		{`import "module/old"`, `import "module/new"`, true},
		{`"old/a.go"`, `"new/a.go"`, true},
		{`"module/oldish"`, `"module/newish"`, false},
		{`"module/hold"`, `"module/hnew"`, false},
		{`"old" old`, `"new" new`, false},
		{`"old" 1`, `"new" 2`, false},
		{`"old"`, ` "new"`, false},
	} {
		if got := followsName(tt.before, tt.after, map[string]string{"old": "new", "old/a.go": "new/a.go"}); got != tt.want {
			t.Errorf("name substitution %q -> %q = %v", tt.before, tt.after, got)
		}
	}
}

// Reject one-sided coverage and re-pairing the residual lines after split
// extraction. Multi-part splits retire their original path even when every
// moved line is accounted for.
func TestSplitCoverageAndOriginalPairs(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	const partA = "part A1\npart A2\npart A3\n"
	const partB = "part B1\npart B2\npart B3\n"
	write("unit/split.go", partA+partB)
	write("unit/large.go", "shared 1\nshared 2\nshared 3\nremaining 1\nremaining 2\nremaining 3\n")
	for i := range 4 {
		write(fmt.Sprintf("source%d_test.go", i), fmt.Sprintf("keep\nextract %d one\nextract %d two\nextract %d three\nold setting\n", i, i, i))
	}
	base := commit()
	remove("unit/split.go")
	remove("unit/large.go")
	write("parts/a.go", partA)
	write("parts/b.go", partB)
	write("other/short.go", "shared 1\nshared 2\nshared 3\n")
	for i := range 4 {
		write(fmt.Sprintf("source%d_test.go", i), "keep\nnew setting\n")
		write(fmt.Sprintf("extract%d.go", i), fmt.Sprintf("extract %d one\nextract %d two\nextract %d three\n", i, i, i))
	}
	head := commit()
	got, err := MeasureHead(git, base, head, testClass, Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Structure.Moves) != 0 || len(got.Structure.Splits) != 5 || len(got.Candidates) != 0 {
		t.Fatalf("split classifications = %+v", got)
	}
	if split := got.Structure.Splits[4]; split.Source != "unit/split.go" || split.Retained || !slices.Equal(split.Destinations, []string{"parts/a.go", "parts/b.go"}) {
		t.Fatalf("deleted-source split = %+v", split)
	}
	if !slices.Equal(changedNames(got.RemainingPaths), []string{"other/short.go", "source0_test.go", "source1_test.go", "source2_test.go", "source3_test.go", "unit/large.go"}) ||
		!slices.Equal(got.Structure.PossibleExtractionDirs, []string{"other", "unit"}) {
		t.Fatalf("remaining = %v, extraction = %v", got.RemainingPaths, got.Structure.PossibleExtractionDirs)
	}
}
